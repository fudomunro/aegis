package syncjobs

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fudomunro/aegis/internal/connectors"
	"github.com/fudomunro/aegis/internal/core/copies"
	"github.com/fudomunro/aegis/internal/kinds"
	"github.com/fudomunro/aegis/internal/library"
	"github.com/fudomunro/aegis/internal/shared"
)

type syncPhotoConn struct {
	photos        []kinds.Photo
	trash         map[string]kinds.Photo
	placed        []kinds.PhotoWriteRequest
	deleted       []kinds.DeleteEntityRef
	metaCalls     int
	listCalls     int
	trashRestored []string
}

func (c *syncPhotoConn) Capabilities() shared.ServiceCapabilities { return shared.ServiceCapabilities{} }
func (c *syncPhotoConn) SystemInstructions(string) string         { return "stub" }
func (c *syncPhotoConn) HandleProxy(http.ResponseWriter, *http.Request, string) {
}

func (c *syncPhotoConn) ListUserPhotos(context.Context) ([]kinds.Photo, bool, error) {
	c.listCalls++
	return append([]kinds.Photo(nil), c.photos...), false, nil
}

func (c *syncPhotoConn) GetPhotoMeta(_ context.Context, id string) (kinds.Photo, bool, error) {
	c.metaCalls++
	for _, p := range c.photos {
		for _, src := range p.Sources {
			if src.ID == id {
				return p, true, nil
			}
		}
	}
	return kinds.Photo{}, false, nil
}

func (c *syncPhotoConn) FetchPhotoBytes(_ context.Context, id string) ([]byte, string, error) {
	return []byte("IMGDATA-" + id), "image/jpeg", nil
}

func (c *syncPhotoConn) PlacePhotos(_ context.Context, reqs []kinds.PhotoWriteRequest) (kinds.PlacePhotosResult, error) {
	var res kinds.PlacePhotosResult
	for _, req := range reqs {
		c.placed = append(c.placed, req)
		id := "dst-" + req.SourceID
		etag := "etag-" + id
		p := req.Photo
		p.Sources = []kinds.PhotoSource{{
			Service: "member",
			ID:      id,
			Extra:   map[string]any{"content_hash": req.ContentSHA256, "etag": etag},
		}}
		c.photos = append(c.photos, p)
		res.Copied++
		res.Placed = append(res.Placed, kinds.PlaceRecord{
			Name:       p.Filename,
			ExternalID: id,
			ETag:       etag,
			MatchedBy:  kinds.PhotoMatchContentHash,
			EntityName: kinds.PhotoItemKey(p),
		})
	}
	return res, nil
}

func (c *syncPhotoConn) DeletePhotos(_ context.Context, refs []kinds.DeleteEntityRef) (kinds.DeleteEntitiesResult, error) {
	var res kinds.DeleteEntitiesResult
	if c.trash == nil {
		c.trash = map[string]kinds.Photo{}
	}
	for _, ref := range refs {
		c.deleted = append(c.deleted, ref)
		next := c.photos[:0]
		found := false
		for _, p := range c.photos {
			match := false
			for _, src := range p.Sources {
				if src.ID == ref.ID {
					match = true
					if ref.ETag != "" {
						liveETag := kinds.ExtraString(src.Extra, "etag")
						if liveETag != "" && liveETag != ref.ETag {
							res.Conflicts = append(res.Conflicts, kinds.PlaceConflict{
								Name:       ref.Name,
								ID:         ref.ID,
								Reason:     "etag mismatch",
								EntityName: ref.EntityName,
							})
							return res, nil
						}
					}
					break
				}
			}
			if match {
				found = true
				c.trash[ref.ID] = p
				continue
			}
			next = append(next, p)
		}
		c.photos = next
		if !found {
			res.AlreadyGone++
		} else {
			res.Deleted++
		}
	}
	return res, nil
}

func (c *syncPhotoConn) RestoreDeletedPhotos(_ context.Context, ids []string) (int, error) {
	restored := 0
	for _, id := range ids {
		c.trashRestored = append(c.trashRestored, id)
		if p, ok := c.trash[id]; ok {
			c.photos = append(c.photos, p)
			delete(c.trash, id)
			restored++
		}
	}
	return restored, nil
}

func photoSyncEnv(t *testing.T, hubConn, memConn *syncPhotoConn) (*fixtureHost, *Runners) {
	t.Helper()
	host := newFixtureHost("https://aegis.example.com")
	host.grants = shared.GrantMap{"photos": shared.AccessFull}
	host.services["hub"] = fixtureService{Name: "Hub", Action: "inject"}
	host.services["member"] = fixtureService{Name: "Member", Action: "inject"}
	host.connectors["hub"] = hubConn
	host.connectors["member"] = memConn
	host.syncGroups["photos"] = fixtureSyncGroup{hub: "hub", members: []string{"hub", "member"}}
	host.syncDeletePolicies = map[string][2]string{"photos": {shared.SyncDeletePolicyManual, ""}}

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "sync.db")
	ledger, err := copies.Open(dbPath)
	if err != nil {
		t.Fatalf("open copies: %v", err)
	}
	t.Cleanup(func() { ledger.Close() })
	jobs, err := OpenJobStore(ledger.DB(), dbPath)
	if err != nil {
		t.Fatalf("open jobs: %v", err)
	}
	conflicts, err := OpenConflictStore(ledger.DB(), dbPath)
	if err != nil {
		t.Fatalf("open conflicts: %v", err)
	}
	tsStore, err := OpenTombstoneStore(ledger.DB(), dbPath)
	if err != nil {
		t.Fatalf("open tombstones: %v", err)
	}

	lib := &library.Handlers{Host: host, Connectors: host.connectors, Copies: ledger}
	runners := &Runners{
		Host:       host,
		Mirror:     lib,
		Connectors: host.connectors,
		Jobs:       jobs,
		Copies:     ledger,
		Conflicts:  conflicts,
		Tombstones: tsStore,
	}
	return host, runners
}

func TestSyncRunner_PhotosConvergeDryRunAndLive(t *testing.T) {
	hubPhoto1 := kinds.Photo{
		TakenAt:  "2024-06-01T10:00:00Z",
		Width:    2000,
		Height:   1500,
		Filename: "p1.jpg",
		EntityID: "sha1:h1",
		Sources:  []kinds.PhotoSource{{Service: "hub", ID: "h1", Canonical: true, Extra: map[string]any{"content_hash": "h1", "etag": "e1"}}},
	}
	hubPhoto2 := kinds.Photo{
		TakenAt:  "2024-06-02T10:00:00Z",
		Width:    2000,
		Height:   1500,
		Filename: "p2.jpg",
		EntityID: "sha1:h2",
		Sources:  []kinds.PhotoSource{{Service: "hub", ID: "h2", Canonical: true, Extra: map[string]any{"content_hash": "h2", "etag": "e2"}}},
	}
	memAlreadyHasP1 := kinds.Photo{
		TakenAt:  "2024-06-01T10:00:00Z",
		Width:    2000,
		Height:   1500,
		Filename: "p1.jpg",
		EntityID: "sha1:h1",
		Sources:  []kinds.PhotoSource{{Service: "member", ID: "m1", Extra: map[string]any{"content_hash": "h1", "etag": "em1"}}},
	}

	hub := &syncPhotoConn{photos: []kinds.Photo{hubPhoto1, hubPhoto2}}
	mem := &syncPhotoConn{photos: []kinds.Photo{memAlreadyHasP1}}
	_, runners := photoSyncEnv(t, hub, mem)
	ctx := context.Background()

	// Dry run classifies without uploading bytes.
	dryJob := SyncJob{
		ID:      "j-dry",
		Kind:    "photos",
		JobType: SyncJobTypeConverge,
		Payload: []byte(`{"dry_run":true}`),
	}
	for i := 0; i < 5; i++ {
		st, err := runners.runPhotoConvergeStep(ctx, dryJob)
		if err != nil {
			t.Fatalf("dry step %d: %v", i, err)
		}
		if st.Done {
			if got, _ := st.Progress["skipped"].(int); got != 1 {
				t.Fatalf("dry skipped (already held) = %v, want 1", st.Progress)
			}
			if got, _ := st.Progress["created"].(int); got != 1 {
				t.Fatalf("dry created = %v, want 1", st.Progress)
			}
			break
		}
		dryJob.Payload = st.Payload
	}
	if len(mem.placed) != 0 {
		t.Fatalf("dry run must not upload bytes, got %d", len(mem.placed))
	}

	// Live converge transfers only missing hubPhoto2 and stamps copy ledger watermarks.
	liveJob := SyncJob{
		ID:      "j-live",
		Kind:    "photos",
		JobType: SyncJobTypeConverge,
		Payload: []byte(`{}`),
	}
	for i := 0; i < 5; i++ {
		st, err := runners.runPhotoConvergeStep(ctx, liveJob)
		if err != nil {
			t.Fatalf("live step %d: %v", i, err)
		}
		if st.Done {
			break
		}
		liveJob.Payload = st.Payload
	}
	if len(mem.placed) != 1 || string(mem.placed[0].Bytes) != "IMGDATA-h2" {
		t.Fatalf("member placed = %+v, want 1 ephemeral upload of h2", mem.placed)
	}
	rows := runners.Copies.List(copies.Filter{Kind: "photos", Service: "member"})
	if len(rows) == 0 {
		t.Fatal("expected copy ledger rows stamped for converged photo")
	}
}

func (r *Runners) runPhotoConvergeStep(ctx context.Context, job SyncJob) (SyncStep, error) {
	cr := &convergeRunner{run: r, kind: "photos", plan: r.planFor("photos")}
	return cr.Run(ctx, job)
}

func TestSyncRunner_PhotosTombstoneCreatePropagateConflictAndRestore(t *testing.T) {
	hubPhoto := kinds.Photo{
		TakenAt:  "2024-06-01T10:00:00Z",
		Width:    2000,
		Height:   1500,
		Filename: "sunset.jpg",
		EntityID: "sha1:sunset1",
		Sources:  []kinds.PhotoSource{{Service: "hub", ID: "h1", Canonical: true, Extra: map[string]any{"content_hash": "sunset1", "etag": "e1"}}},
	}
	memPhoto := kinds.Photo{
		TakenAt:  "2024-06-01T10:00:00Z",
		Width:    2000,
		Height:   1500,
		Filename: "sunset.jpg",
		EntityID: "sha1:sunset1",
		Sources:  []kinds.PhotoSource{{Service: "member", ID: "m1", Extra: map[string]any{"content_hash": "sunset1", "etag": "em1"}}},
	}
	hub := &syncPhotoConn{photos: []kinds.Photo{hubPhoto}}
	mem := &syncPhotoConn{photos: []kinds.Photo{memPhoto}}
	_, runners := photoSyncEnv(t, hub, mem)
	ctx := context.Background()

	// Stamp member copy row so deletePropagateRunner knows memberID="m1" and etag="em1".
	runners.Mirror.RecordMirrorItemCopy("photos", kinds.PhotoItemKey(hubPhoto), "member", "m1", "sunset.jpg", "em1")

	// 1. Delete on hub + record tombstone + propagate to member.
	created, err := runners.CreateTombstone(ctx, SyncTombstoneCreateRequest{
		Kind:          "photos",
		SourceService: "hub",
		SourceID:      "h1",
		EntityKey:     "photos:hub:h1",
		Subject:       "sunset.jpg",
		DeleteOnHub:   true,
		Propagate:     true,
	})
	if err != nil {
		t.Fatalf("CreateTombstone: %v", err)
	}
	if !created.HubDeleted || len(hub.photos) != 0 || created.PropagationJob == nil {
		t.Fatalf("CreateTombstone = %+v", created)
	}
	// Snapshot must contain metadata only, never image bytes.
	if strings.Contains(string(created.Tombstone.Snapshot), "IMGDATA") {
		t.Fatalf("tombstone snapshot must never contain photo bytes: %s", created.Tombstone.Snapshot)
	}

	// Run delete_propagate job step.
	dr := &deletePropagateRunner{run: runners}
	job := *created.PropagationJob
	for i := 0; i < 5; i++ {
		st, derr := dr.Run(ctx, job)
		if derr != nil {
			t.Fatalf("delete propagate step %d: %v", i, derr)
		}
		if st.Done {
			break
		}
		job.Payload = st.Payload
	}
	if len(mem.photos) != 0 || len(mem.deleted) != 1 || mem.deleted[0].ID != "m1" {
		t.Fatalf("member after delete propagation: photos=%d deleted=%+v", len(mem.photos), mem.deleted)
	}

	// 2. Restore tombstone — restores from Immich-style trash without storing bytes in Aegis!
	restored, err := runners.RestoreTombstone(ctx, created.Tombstone.ID, RestoreTombstoneRequest{})
	if err != nil {
		t.Fatalf("RestoreTombstone: %v", err)
	}
	if restored.Tombstone.Status != shared.TombstoneStatusRestored || len(hub.photos) != 1 {
		t.Fatalf("RestoreTombstone = %+v hub.photos=%d", restored, len(hub.photos))
	}

	// 3. Diverged member copy raises delete conflict instead of silently deleting.
	memDiverged := memPhoto
	memDiverged.Sources = []kinds.PhotoSource{{Service: "member", ID: "m1", Extra: map[string]any{"etag": "em-EDITED"}}}
	mem.photos = []kinds.Photo{memDiverged}
	runners.Mirror.RecordMirrorItemCopy("photos", kinds.PhotoItemKey(hubPhoto), "member", "m1", "sunset.jpg", "em1")

	created2, err := runners.CreateTombstone(ctx, SyncTombstoneCreateRequest{
		Kind:          "photos",
		SourceService: "hub",
		SourceID:      "h1",
		EntityKey:     "photos:hub:h1",
		Subject:       "sunset.jpg",
		DeleteOnHub:   true,
		Propagate:     true,
	})
	if err != nil {
		t.Fatalf("CreateTombstone 2: %v", err)
	}
	job2 := *created2.PropagationJob
	for i := 0; i < 5; i++ {
		st, derr := dr.Run(ctx, job2)
		if derr != nil {
			t.Fatalf("delete propagate 2 step %d: %v", i, derr)
		}
		if st.Done {
			break
		}
		job2.Payload = st.Payload
	}
	// Diverged member copy must STILL exist (not deleted silently) and tombstone must be partial.
	if len(mem.photos) != 1 {
		t.Fatalf("diverged member photo must not be deleted silently: remaining=%d", len(mem.photos))
	}
	ts2, _ := runners.Tombstones.Get(created2.Tombstone.ID)
	if ts2.MemberStates["member"].Status != shared.TombstoneMemberConflicted {
		t.Fatalf("member tombstone state = %+v, want conflicted", ts2.MemberStates)
	}
	// Force accept resolves the delete conflict by forcing deletion on member.
	cfList := runners.Conflicts.List(ConflictFilter{Status: ConflictStatusOpen, Kind: "photos"})
	if len(cfList) != 1 {
		t.Fatalf("expected 1 open photo delete conflict, got %d", len(cfList))
	}
	if _, err := runners.ResolveConflict(ctx, cfList[0].ID, true); err != nil {
		t.Fatalf("ResolveConflict(force accept): %v", err)
	}
	if len(mem.photos) != 0 {
		t.Fatalf("forced delete conflict accept should remove diverged member copy, remaining=%d", len(mem.photos))
	}
}

func TestPhotoChecker_MetaAndListAndChained(t *testing.T) {
	p1 := kinds.Photo{
		TakenAt:  "2024-06-01T10:00:00Z",
		Filename: "a.jpg",
		EntityID: "sha1:abc",
		Sources:  []kinds.PhotoSource{{Service: "immich", ID: "a1", Extra: map[string]any{"etag": "e1", "content_hash": "abc"}}},
	}
	immich := &syncPhotoConn{photos: []kinds.Photo{p1}}
	run := &Runners{Connectors: map[string]connectors.ServiceConnector{"immich": immich}}
	checkers := newCheckerRegistry(run)
	chk, ok := checkers.For("immich")
	if !ok {
		t.Fatal("expected photoChecker registered for immich")
	}

	ctx := context.Background()
	// 1. In-sync via cheap PhotoMetaProvider (no list walk).
	cur, exists, checked, err := chk.Check(ctx, copies.Record{Kind: "photos", Service: "immich", ExternalID: "a1"})
	if err != nil || !checked || !exists || cur.ETag != "e1" || cur.ContentHash != "sha1:abc" || immich.metaCalls != 1 || immich.listCalls != 0 {
		t.Fatalf("Check(a1) = (%+v, %v, %v, %v) metaCalls=%d listCalls=%d", cur, exists, checked, err, immich.metaCalls, immich.listCalls)
	}

	// 2. Missing photo reports exists=false, ok=true.
	_, exists, checked, err = chk.Check(ctx, copies.Record{Kind: "photos", Service: "immich", ExternalID: "gone"})
	if err != nil || !checked || exists {
		t.Fatalf("Check(gone) = (exists=%v, ok=%v, err=%v)", exists, checked, err)
	}

	// 3. Collection row uses cached list.
	cur, exists, checked, err = chk.Check(ctx, copies.Record{Kind: "photos", Service: "immich"})
	if err != nil || !checked || !exists || cur.ItemCount != 1 {
		t.Fatalf("Check(collection) = (%+v, %v, %v, %v)", cur, exists, checked, err)
	}

	// 4. Non-photo rows return ok=false.
	if _, _, ok, _ := chk.Check(ctx, copies.Record{Kind: "contacts", Service: "immich", ExternalID: "c1"}); ok {
		t.Fatal("photoChecker must skip non-photos rows")
	}

	// 5. List-only photo provider (no PhotoMetaProvider) + truncated list skipped.
	p1RO := kinds.Photo{
		TakenAt:  "2024-06-01T10:00:00Z",
		Filename: "a.jpg",
		EntityID: "sha1:abc",
		Sources:  []kinds.PhotoSource{{Service: "ro", ID: "a1", Extra: map[string]any{"etag": "e1", "content_hash": "abc"}}},
	}
	roPhoto := &roPhotoProviderStub{photos: []kinds.Photo{p1RO}, truncated: true}
	runRO := &Runners{Connectors: map[string]connectors.ServiceConnector{"ro": roPhoto}}
	chkRO, _ := newCheckerRegistry(runRO).For("ro")
	if _, _, ok, err := chkRO.Check(ctx, copies.Record{Kind: "photos", Service: "ro", ExternalID: "a1"}); err != nil || ok {
		t.Fatalf("truncated list must be unchecked: ok=%v err=%v", ok, err)
	}
	roPhotoOK := &roPhotoProviderStub{photos: []kinds.Photo{p1RO}, truncated: false}
	runROOK := &Runners{Connectors: map[string]connectors.ServiceConnector{"ro": roPhotoOK}}
	chkROOK, _ := newCheckerRegistry(runROOK).For("ro")
	if cur, exists, ok, err := chkROOK.Check(ctx, copies.Record{Kind: "photos", Service: "ro", ExternalID: "a1"}); err != nil || !ok || !exists || cur.ETag != "e1" {
		t.Fatalf("untruncated list Check = (%+v, %v, %v, %v)", cur, exists, ok, err)
	}

	// 6. Chained checker handles service implementing both ContactProvider and PhotoProvider (like Bluesky).
	p1Both := kinds.Photo{
		TakenAt:  "2024-06-01T10:00:00Z",
		Filename: "a.jpg",
		EntityID: "sha1:abc",
		Sources:  []kinds.PhotoSource{{Service: "both", ID: "a1", Extra: map[string]any{"etag": "e1", "content_hash": "abc"}}},
	}
	both := &contactAndPhotoStub{photos: []kinds.Photo{p1Both}}
	runBoth := &Runners{Connectors: map[string]connectors.ServiceConnector{"both": both}}
	chkBoth, ok := newCheckerRegistry(runBoth).For("both")
	if !ok {
		t.Fatal("expected chained checker for service providing contacts + photos")
	}
	if cur, exists, ok, err := chkBoth.Check(ctx, copies.Record{Kind: "photos", Service: "both", ExternalID: "a1"}); err != nil || !ok || !exists || cur.ETag != "e1" {
		t.Fatalf("chained photo check = (%+v, %v, %v, %v)", cur, exists, ok, err)
	}
	if _, exists, ok, err := chkBoth.Check(ctx, copies.Record{Kind: "contacts", Service: "both"}); err != nil || !ok || !exists {
		t.Fatalf("chained contact check = (exists=%v, ok=%v, err=%v)", exists, ok, err)
	}
}

type roPhotoProviderStub struct {
	photos    []kinds.Photo
	truncated bool
}

func (*roPhotoProviderStub) Capabilities() shared.ServiceCapabilities { return shared.ServiceCapabilities{} }
func (*roPhotoProviderStub) SystemInstructions(string) string         { return "ro" }
func (*roPhotoProviderStub) HandleProxy(http.ResponseWriter, *http.Request, string) {
}
func (s *roPhotoProviderStub) ListUserPhotos(context.Context) ([]kinds.Photo, bool, error) {
	return s.photos, s.truncated, nil
}

type contactAndPhotoStub struct {
	photos []kinds.Photo
}

func (*contactAndPhotoStub) Capabilities() shared.ServiceCapabilities { return shared.ServiceCapabilities{} }
func (*contactAndPhotoStub) SystemInstructions(string) string         { return "both" }
func (*contactAndPhotoStub) HandleProxy(http.ResponseWriter, *http.Request, string) {
}
func (*contactAndPhotoStub) ListUserContacts(context.Context) ([]kinds.Contact, bool, error) {
	return []kinds.Contact{{Name: "Ada", Sources: []kinds.ContactSource{{Service: "both", ID: "c1"}}}}, false, nil
}
func (s *contactAndPhotoStub) ListUserPhotos(context.Context) ([]kinds.Photo, bool, error) {
	return s.photos, false, nil
}

func TestSyncRunner_PhotosMemberExtrasAdoptOntoHub(t *testing.T) {
	hubPhoto := kinds.Photo{
		TakenAt:  "2024-06-01T10:00:00Z",
		Filename: "hub.jpg",
		EntityID: "sha1:h1",
		Sources:  []kinds.PhotoSource{{Service: "hub", ID: "h1", Canonical: true, Extra: map[string]any{"content_hash": "h1"}}},
	}
	memExtra := kinds.Photo{
		TakenAt:  "2024-06-02T10:00:00Z",
		Filename: "mem-extra.jpg",
		EntityID: "sha1:m2",
		Sources:  []kinds.PhotoSource{{Service: "member", ID: "m2", Extra: map[string]any{"content_hash": "m2"}}},
	}
	hub := &syncPhotoConn{photos: []kinds.Photo{hubPhoto}}
	mem := &syncPhotoConn{photos: []kinds.Photo{memExtra}}
	_, runners := photoSyncEnv(t, hub, mem)

	// Verify payload JSON round-trip does not contain bytes.
	b, _ := json.Marshal(hubPhoto)
	if strings.Contains(string(b), "bytes") {
		t.Fatalf("neutral photo JSON should not contain bytes: %s", b)
	}

	// Adopting member extras onto hub works via MemberExtras.
	plan := runners.planFor("photos")
	_, adopt, err := plan.MemberExtras(context.Background(), "hub", "member", "", "")
	if err != nil {
		t.Fatalf("MemberExtras: %v", err)
	}
	if err := adopt(context.Background()); err != nil {
		t.Fatalf("adopt: %v", err)
	}
	if len(hub.placed) != 1 || hub.placed[0].SourceID != "m2" {
		t.Fatalf("hub placed = %+v, want m2 adopted", hub.placed)
	}
}

func TestPhotoChecker_HelpersAndServicesAndHubDeleteDetect(t *testing.T) {
	// chainedChecker.Services() and photoFreshnessETag/Hash variants.
	cc := &chainedChecker{service: "bluesky"}
	if svcs := cc.Services(); len(svcs) != 1 || svcs[0] != "bluesky" {
		t.Fatalf("chainedChecker.Services = %v", svcs)
	}
	if got := photoFreshnessETag(kinds.Photo{Sources: []kinds.PhotoSource{{Service: "s", Extra: map[string]any{"updated_at": "u2"}}}}, "s"); got != "u2" {
		t.Fatalf("etag updated_at = %q", got)
	}
	if got := photoFreshnessETag(kinds.Photo{Sources: []kinds.PhotoSource{{Service: "s", Extra: map[string]any{"content_hash": "ABC"}}}}, "s"); got != "abc" {
		t.Fatalf("etag content_hash = %q", got)
	}
	if got := photoFreshnessHash(kinds.Photo{EntityID: "plainhash"}); got != "plainhash" {
		t.Fatalf("hash plain = %q", got)
	}
	if got := photoFreshnessHash(kinds.Photo{}); got != "" {
		t.Fatalf("hash empty = %q", got)
	}

	// Hub deletion detection records a pending hub_detect tombstone when a
	// previously converged photo disappears from a complete non-truncated hub.
	hubPhoto := kinds.Photo{
		TakenAt:  "2024-06-01T10:00:00Z",
		Filename: "gone-on-hub.jpg",
		EntityID: "sha1:gone1",
		Sources:  []kinds.PhotoSource{{Service: "hub", ID: "h-gone", Canonical: true, Extra: map[string]any{"content_hash": "gone1"}}},
	}
	hub := &syncPhotoConn{photos: nil}
	mem := &syncPhotoConn{photos: []kinds.Photo{{
		TakenAt:  "2024-06-01T10:00:00Z",
		Filename: "gone-on-hub.jpg",
		EntityID: "sha1:gone1",
		Sources:  []kinds.PhotoSource{{Service: "member", ID: "m-gone", Extra: map[string]any{"content_hash": "gone1"}}},
	}}}
	_, runners := photoSyncEnv(t, hub, mem)
	runners.Mirror.RecordMirrorItemCopy("photos", kinds.PhotoItemKey(hubPhoto), "member", "m-gone", "gone-on-hub.jpg", "e1")

	plan := runners.planFor("photos")
	runners.detectHubDeletions(context.Background(), "photos", "hub", "member", plan, false)
	tsList := runners.Tombstones.List(TombstoneFilter{Kind: "photos", Service: "hub", Status: shared.TombstoneStatusPending})
	if len(tsList) != 1 || tsList[0].Source != shared.TombstoneSourceHubDetect {
		t.Fatalf("expected pending hub_detect tombstone for deleted hub photo, got %+v", tsList)
	}
}
