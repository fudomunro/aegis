package hygiene

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/fudomunro/aegis/internal/shared"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := OpenStore(nil, filepath.Join(t.TempDir(), "hygiene.db"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestStore_DisabledAndNilFailOpen(t *testing.T) {
	disabled, err := OpenStore(nil, "")
	if err != nil {
		t.Fatalf("OpenStore empty: %v", err)
	}
	if disabled.Enabled() || disabled.Path() != "" || disabled.DB() != nil {
		t.Fatalf("expected disabled store: enabled=%v path=%q", disabled.Enabled(), disabled.Path())
	}
	if err := disabled.Close(); err != nil {
		t.Fatalf("disabled Close: %v", err)
	}

	var nilStore *Store
	for _, s := range []*Store{disabled, nilStore} {
		if s.Enabled() || s.Path() != "" || s.DB() != nil {
			t.Fatal("nil/disabled store must report disabled")
		}
		if err := s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		// Reads fail open.
		if _, ok := s.GetCheckConfig("svc", "chk"); ok {
			t.Fatal("GetCheckConfig must fail open")
		}
		if got := s.ListCheckConfigs(); got != nil {
			t.Fatalf("ListCheckConfigs = %v, want nil", got)
		}
		if _, ok := s.GetOpportunity("id1"); ok {
			t.Fatal("GetOpportunity must fail open")
		}
		if got := s.ListOpportunities(OpportunityFilter{}); got != nil {
			t.Fatalf("ListOpportunities = %v, want nil", got)
		}
		if got := s.PendingCountsByCheck(); got != nil {
			t.Fatalf("PendingCountsByCheck = %v, want nil", got)
		}
		if got := s.PendingCount("svc", "chk"); got != 0 {
			t.Fatalf("PendingCount = %d, want 0", got)
		}
		// Writes return ErrStoreDisabled.
		if _, err := s.SaveCheckConfig(shared.HygieneCheckConfig{Service: "svc", CheckID: "chk"}); !errors.Is(err, ErrStoreDisabled) {
			t.Fatalf("SaveCheckConfig err = %v, want ErrStoreDisabled", err)
		}
		if _, err := s.RecordCheckRun("svc", "chk", time.Now(), "", ""); !errors.Is(err, ErrStoreDisabled) {
			t.Fatalf("RecordCheckRun err = %v, want ErrStoreDisabled", err)
		}
		if _, err := s.SyncCheckOpportunities("svc", "chk", "k", nil); !errors.Is(err, ErrStoreDisabled) {
			t.Fatalf("SyncCheckOpportunities err = %v, want ErrStoreDisabled", err)
		}
		if _, err := s.UpsertOpportunity(shared.CleanupOpportunity{}); !errors.Is(err, ErrStoreDisabled) {
			t.Fatalf("UpsertOpportunity err = %v, want ErrStoreDisabled", err)
		}
		if _, err := s.DismissOpportunity("x"); !errors.Is(err, ErrStoreDisabled) {
			t.Fatalf("DismissOpportunity err = %v, want ErrStoreDisabled", err)
		}
		if _, err := s.MarkOpportunityApplying("x"); !errors.Is(err, ErrStoreDisabled) {
			t.Fatalf("MarkOpportunityApplying err = %v, want ErrStoreDisabled", err)
		}
		if _, err := s.MarkOpportunityApplied("x"); !errors.Is(err, ErrStoreDisabled) {
			t.Fatalf("MarkOpportunityApplied err = %v, want ErrStoreDisabled", err)
		}
		if _, err := s.MarkOpportunityFailed("x", "boom"); !errors.Is(err, ErrStoreDisabled) {
			t.Fatalf("MarkOpportunityFailed err = %v, want ErrStoreDisabled", err)
		}
		if _, err := s.RestoreOpportunityPending("x"); !errors.Is(err, ErrStoreDisabled) {
			t.Fatalf("RestoreOpportunityPending err = %v, want ErrStoreDisabled", err)
		}
	}
}

func TestStore_CoLocatedSharedDB(t *testing.T) {
	path := filepath.Join(t.TempDir(), "copy_ledger.db")
	sharedDB, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	sharedDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sharedDB.Close() })

	s, err := OpenStore(sharedDB, path)
	if err != nil {
		t.Fatalf("OpenStore shared: %v", err)
	}
	if !s.Enabled() || s.Path() != path {
		t.Fatalf("shared store enabled=%v path=%q", s.Enabled(), s.Path())
	}
	if _, err := s.SaveCheckConfig(shared.HygieneCheckConfig{
		Service: "svc",
		CheckID: "chk",
		Enabled: true,
	}); err != nil {
		t.Fatalf("SaveCheckConfig: %v", err)
	}
	// Closing hygiene store must NOT close the shared handle.
	if err := s.Close(); err != nil {
		t.Fatalf("Close shared: %v", err)
	}
	var count int
	if err := sharedDB.QueryRow(`SELECT COUNT(*) FROM hygiene_check_configs`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("sharedDB query after Close: count=%d err=%v", count, err)
	}

	// Standalone open error on invalid path.
	if _, err := OpenStore(nil, filepath.Join(t.TempDir(), "bad\x00path", "x.db")); err == nil {
		t.Fatal("expected error for invalid path")
	}
}

func TestStore_CheckConfigLifecycle(t *testing.T) {
	s := openTestStore(t)
	t0 := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return t0 }

	// Validation errors.
	if _, err := s.SaveCheckConfig(shared.HygieneCheckConfig{Service: "", CheckID: "c"}); err == nil {
		t.Fatal("missing service must fail")
	}
	if _, err := s.SaveCheckConfig(shared.HygieneCheckConfig{Service: "s", CheckID: ""}); err == nil {
		t.Fatal("missing check_id must fail")
	}
	if _, err := s.SaveCheckConfig(shared.HygieneCheckConfig{Service: "s", CheckID: "c", EverySeconds: -10}); err == nil {
		t.Fatal("negative cadence must fail")
	}
	if _, err := s.RecordCheckRun("", "c", t0, "", ""); err == nil {
		t.Fatal("RecordCheckRun missing service must fail")
	}

	// Save initial config.
	saved, err := s.SaveCheckConfig(shared.HygieneCheckConfig{
		Service:      "svc-a",
		CheckID:      "dup-1",
		Enabled:      true,
		Rules:        map[string]any{"threshold": 85, "flag": true},
		EverySeconds: 3600,
	})
	if err != nil {
		t.Fatalf("SaveCheckConfig: %v", err)
	}
	if !saved.Enabled || saved.EverySeconds != 3600 || saved.Rules["threshold"] != float64(85) && saved.Rules["threshold"] != 85 {
		t.Fatalf("unexpected saved config: %+v", saved)
	}
	if !saved.CreatedAt.Equal(t0) || !saved.UpdatedAt.Equal(t0) {
		t.Fatalf("timestamps: created=%v updated=%v", saved.CreatedAt, saved.UpdatedAt)
	}

	// Record a run, then update rules/cadence — run metadata and CreatedAt must be preserved!
	t1 := t0.Add(10 * time.Minute)
	s.now = func() time.Time { return t1 }
	ranAt := t0.Add(5 * time.Minute)
	ran, err := s.RecordCheckRun("svc-a", "dup-1", ranAt, "temporary upstream error", "job-99")
	if err != nil {
		t.Fatalf("RecordCheckRun: %v", err)
	}
	if !ran.Enabled || !ran.LastRunAt.Equal(ranAt) || ran.LastError != "temporary upstream error" || ran.LastJobID != "job-99" {
		t.Fatalf("unexpected run config: %+v", ran)
	}

	t2 := t0.Add(20 * time.Minute)
	s.now = func() time.Time { return t2 }
	updated, err := s.SaveCheckConfig(shared.HygieneCheckConfig{
		Service:      "svc-a",
		CheckID:      "dup-1",
		Enabled:      false,
		Rules:        map[string]any{"threshold": 90},
		EverySeconds: 0,
	})
	if err != nil {
		t.Fatalf("update SaveCheckConfig: %v", err)
	}
	if updated.Enabled {
		t.Fatal("expected Enabled=false after update")
	}
	if !updated.CreatedAt.Equal(t0) || !updated.UpdatedAt.Equal(t2) {
		t.Fatalf("timestamps not preserved/updated: created=%v updated=%v", updated.CreatedAt, updated.UpdatedAt)
	}
	if !updated.LastRunAt.Equal(ranAt) || updated.LastError != "temporary upstream error" || updated.LastJobID != "job-99" {
		t.Fatalf("run metadata clobbered on SaveCheckConfig: %+v", updated)
	}

	// RecordCheckRun on an unseen (service, check_id) creates a disabled row with run metadata.
	t3 := t0.Add(30 * time.Minute)
	s.now = func() time.Time { return t3 }
	runCreated, err := s.RecordCheckRun("svc-b", "dup-2", time.Time{}, "boom", "")
	if err != nil {
		t.Fatalf("RecordCheckRun new: %v", err)
	}
	if runCreated.Enabled || !runCreated.LastRunAt.Equal(t3) || runCreated.LastError != "boom" {
		t.Fatalf("unexpected runCreated: %+v", runCreated)
	}

	// List is sorted by (service, check_id).
	list := s.ListCheckConfigs()
	if len(list) != 2 || list[0].Service != "svc-a" || list[1].Service != "svc-b" {
		t.Fatalf("ListCheckConfigs = %+v", list)
	}
}

func TestStore_SyncCheckOpportunities_AllSemantics(t *testing.T) {
	s := openTestStore(t)
	clock := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return clock }

	// Validation errors.
	if _, err := s.SyncCheckOpportunities("", "chk", "items", nil); err == nil {
		t.Fatal("missing service must fail")
	}
	if _, err := s.SyncCheckOpportunities("svc", "", "items", nil); err == nil {
		t.Fatal("missing check_id must fail")
	}
	if _, err := s.SyncCheckOpportunities("svc", "chk", "", nil); err == nil {
		t.Fatal("missing kind must fail")
	}
	if _, err := s.SyncCheckOpportunities("svc", "chk", "items", []shared.CleanupOpportunity{{Summary: "no fp"}}); err == nil {
		t.Fatal("missing fingerprint must fail")
	}
	if _, err := s.SyncCheckOpportunities("svc", "chk", "items", []shared.CleanupOpportunity{{Fingerprint: "fp"}}); err == nil {
		t.Fatal("missing summary must fail")
	}

	// Seed another check's pending opportunity to ensure scoped stale cleanup.
	other, err := s.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc", Kind: "items", CheckID: "other-check", Fingerprint: "other-fp", Summary: "Keep me",
	})
	if err != nil || other.ID == "" {
		t.Fatalf("seed other check: %+v err=%v", other, err)
	}

	// Run 1: detect 3 opportunities (fp-keep, fp-dismiss, fp-stale) plus duplicate fp-keep.
	clock = clock.Add(time.Minute)
	run1, err := s.SyncCheckOpportunities("svc", "dup-items", "items", []shared.CleanupOpportunity{
		{
			Fingerprint: "fp-keep",
			Summary:     "Initial summary",
			Reason:      "initial reason",
			Items:       []shared.HygieneItemRef{{ID: "1", Label: "One"}},
			ActionLabel: "Merge",
		},
		{
			Fingerprint: "fp-dismiss",
			Summary:     "Dismiss me",
			Items:       []shared.HygieneItemRef{{ID: "2", Label: "Two"}},
		},
		{
			Fingerprint: "fp-stale",
			Summary:     "Will disappear",
		},
		{
			Fingerprint: "fp-keep", // duplicate in same batch — ignored
			Summary:     "Duplicate in batch",
		},
	})
	if err != nil {
		t.Fatalf("run 1: %v", err)
	}
	if len(run1) != 3 {
		t.Fatalf("run1 count = %d, want 3: %+v", len(run1), run1)
	}
	byFP := func(list []shared.CleanupOpportunity) map[string]shared.CleanupOpportunity {
		m := make(map[string]shared.CleanupOpportunity, len(list))
		for _, o := range list {
			m[o.Fingerprint] = o
		}
		return m
	}
	m1 := byFP(run1)
	for _, fp := range []string{"fp-keep", "fp-dismiss", "fp-stale"} {
		if m1[fp].Status != shared.HygieneStatusPending || m1[fp].ID == "" {
			t.Fatalf("expected pending with id for %s: %+v", fp, m1[fp])
		}
	}
	if m1["fp-keep"].Summary != "Initial summary" {
		t.Fatalf("duplicate in batch overwrote summary: %q", m1["fp-keep"].Summary)
	}
	keepID := m1["fp-keep"].ID
	keepDetectedAt := m1["fp-keep"].DetectedAt
	dismissID := m1["fp-dismiss"].ID

	// Dismiss fp-dismiss; mark fp-stale as applied (we'll also test a separate applied and failed).
	clock = clock.Add(time.Minute)
	if _, err := s.DismissOpportunity(dismissID); err != nil {
		t.Fatalf("dismiss: %v", err)
	}
	// Upsert and apply a separate fp-applied opportunity.
	clock = clock.Add(time.Minute)
	appliedOpp, err := s.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc", Kind: "items", CheckID: "dup-items", Fingerprint: "fp-applied", Summary: "Already applied",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.MarkOpportunityApplying(appliedOpp.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MarkOpportunityApplied(appliedOpp.ID); err != nil {
		t.Fatal(err)
	}
	// Upsert and fail a separate fp-failed opportunity.
	clock = clock.Add(time.Minute)
	failedOpp, err := s.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc", Kind: "items", CheckID: "dup-items", Fingerprint: "fp-failed", Summary: "Failed before",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.MarkOpportunityFailed(failedOpp.ID, "upstream 503"); err != nil {
		t.Fatal(err)
	}

	// Run 2:
	// - fp-keep is still pending with updated summary/items -> updated in place (same ID & DetectedAt)
	// - fp-dismiss is re-detected -> stays dismissed (NOT resurrected!)
	// - fp-applied is no longer detected -> stays in history (NOT deleted!)
	// - fp-failed is no longer detected -> stays in history (NOT deleted!)
	// - fp-stale is still pending but no longer detected -> DELETED!
	// - fp-new is newly detected -> inserted as pending!
	clock = clock.Add(time.Minute)
	run2, err := s.SyncCheckOpportunities("svc", "dup-items", "items", []shared.CleanupOpportunity{
		{
			Fingerprint: "fp-keep",
			Summary:     "Updated summary",
			Reason:      "updated reason",
			Items:       []shared.HygieneItemRef{{ID: "1", Label: "One"}, {ID: "3", Label: "Three"}},
			ActionLabel: "Merge both",
		},
		{
			Fingerprint: "fp-dismiss",
			Summary:     "Tried to resurrect dismissed",
		},
		{
			Fingerprint: "fp-new",
			Summary:     "Brand new opportunity",
		},
	})
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	m2 := byFP(run2)
	if len(m2) != 5 {
		t.Fatalf("run2 count = %d, want 5 (keep, dismiss, applied, failed, new): %+v", len(m2), m2)
	}

	// Pending item updated in place.
	kept := m2["fp-keep"]
	if kept.ID != keepID || !kept.DetectedAt.Equal(keepDetectedAt) || kept.Summary != "Updated summary" || len(kept.Items) != 2 {
		t.Fatalf("pending update failed: %+v", kept)
	}
	// Dismissed stayed dismissed with original summary.
	dis := m2["fp-dismiss"]
	if dis.Status != shared.HygieneStatusDismissed || dis.Summary != "Dismiss me" || dis.ID != dismissID {
		t.Fatalf("dismissed opportunity was not preserved: %+v", dis)
	}
	// Applied and failed history stayed intact.
	if m2["fp-applied"].Status != shared.HygieneStatusApplied || m2["fp-applied"].ID != appliedOpp.ID {
		t.Fatalf("applied history lost: %+v", m2["fp-applied"])
	}
	if m2["fp-failed"].Status != shared.HygieneStatusFailed || m2["fp-failed"].Error != "upstream 503" {
		t.Fatalf("failed history lost: %+v", m2["fp-failed"])
	}
	// Stale pending removed.
	if _, exists := m2["fp-stale"]; exists {
		t.Fatalf("stale pending opportunity was not deleted: %+v", m2["fp-stale"])
	}
	// New opportunity inserted as pending.
	if m2["fp-new"].Status != shared.HygieneStatusPending || m2["fp-new"].ID == "" {
		t.Fatalf("new opportunity not pending: %+v", m2["fp-new"])
	}
	// Other check's pending row untouched.
	if _, ok := s.GetOpportunity(other.ID); !ok {
		t.Fatal("stale cleanup leaked into another check_id")
	}

	// Pending counts.
	if got := s.PendingCount("svc", "dup-items"); got != 2 {
		t.Fatalf("PendingCount = %d, want 2", got)
	}
	counts := s.PendingCountsByCheck()
	if counts[CheckKey{Service: "svc", CheckID: "dup-items"}] != 2 || counts[CheckKey{Service: "svc", CheckID: "other-check"}] != 1 {
		t.Fatalf("PendingCountsByCheck = %+v", counts)
	}

	// Filtering.
	pendingOnly := s.ListOpportunities(OpportunityFilter{Service: "svc", CheckID: "dup-items", Status: shared.HygieneStatusPending})
	if len(pendingOnly) != 2 {
		t.Fatalf("pending filter = %d, want 2", len(pendingOnly))
	}
	dismissedOnly := s.ListOpportunities(OpportunityFilter{Kind: "items", Status: shared.HygieneStatusDismissed})
	if len(dismissedOnly) != 1 || dismissedOnly[0].ID != dismissID {
		t.Fatalf("dismissed filter = %+v", dismissedOnly)
	}
}

func TestStore_TransitionsAndEdgeCases(t *testing.T) {
	s := openTestStore(t)
	if _, err := s.UpsertOpportunity(shared.CleanupOpportunity{Service: "svc", Kind: "k", CheckID: "c", Fingerprint: "f"}); err == nil {
		t.Fatal("missing summary must fail")
	}
	if _, ok := s.GetOpportunity(""); ok {
		t.Fatal("empty id must miss")
	}
	if _, err := s.DismissOpportunity("missing"); !errors.Is(err, ErrOpportunityNotFound) {
		t.Fatalf("missing dismiss err = %v", err)
	}

	opp, err := s.UpsertOpportunity(shared.CleanupOpportunity{
		ID:            "custom-id-1",
		Service:       "svc",
		Kind:          "items",
		CheckID:       "chk",
		Fingerprint:   "fp-1",
		Summary:       "First",
		ActionPayload: map[string]any{"target": "a"},
	})
	if err != nil || opp.ID != "custom-id-1" {
		t.Fatalf("upsert custom id: %+v err=%v", opp, err)
	}

	// Applying -> Restore to pending -> Applying -> Failed -> Retry Applying -> Applied.
	if _, err := s.MarkOpportunityApplying(opp.ID); err != nil {
		t.Fatalf("apply start: %v", err)
	}
	if _, err := s.RestoreOpportunityPending(opp.ID); err != nil {
		t.Fatalf("restore pending: %v", err)
	}
	if _, err := s.RestoreOpportunityPending(opp.ID); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("restore from pending err = %v, want ErrInvalidTransition", err)
	}
	if _, err := s.MarkOpportunityApplying(opp.ID); err != nil {
		t.Fatalf("apply start 2: %v", err)
	}
	failed, err := s.MarkOpportunityFailed(opp.ID, "rate limited")
	if err != nil || failed.Status != shared.HygieneStatusFailed || failed.Error != "rate limited" {
		t.Fatalf("mark failed: %+v err=%v", failed, err)
	}
	if _, err := s.MarkOpportunityApplying(opp.ID); err != nil {
		t.Fatalf("retry applying from failed: %v", err)
	}
	applied, err := s.MarkOpportunityApplied(opp.ID)
	if err != nil || applied.Status != shared.HygieneStatusApplied || applied.Error != "" || applied.ResolvedAt.IsZero() {
		t.Fatalf("mark applied: %+v err=%v", applied, err)
	}

	// Terminal applied state rejects further transitions.
	if _, err := s.DismissOpportunity(opp.ID); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("dismiss applied err = %v, want ErrInvalidTransition", err)
	}
	if _, err := s.MarkOpportunityApplying(opp.ID); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("re-apply applied err = %v, want ErrInvalidTransition", err)
	}
	if _, err := s.MarkOpportunityFailed(opp.ID, "x"); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("fail applied err = %v, want ErrInvalidTransition", err)
	}

	// Failed -> Dismissed + idempotent re-dismiss.
	opp2, err := s.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc", Kind: "items", CheckID: "chk", Fingerprint: "fp-2", Summary: "Second",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.MarkOpportunityFailed(opp2.ID, "err"); err != nil {
		t.Fatal(err)
	}
	dis, err := s.DismissOpportunity(opp2.ID)
	if err != nil || dis.Status != shared.HygieneStatusDismissed {
		t.Fatalf("dismiss failed: %+v err=%v", dis, err)
	}
	disAgain, err := s.DismissOpportunity(opp2.ID)
	if err != nil || disAgain.Status != shared.HygieneStatusDismissed {
		t.Fatalf("idempotent dismiss: %+v err=%v", disAgain, err)
	}

	// Failed row re-detected in SyncCheckOpportunities stays failed (history intact).
	_, err = s.SyncCheckOpportunities("svc", "chk", "items", []shared.CleanupOpportunity{
		{Fingerprint: "fp-1", Summary: "Re-seen applied"},
		{Fingerprint: "fp-2", Summary: "Re-seen dismissed"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := s.GetOpportunity(opp.ID); !ok || got.Status != shared.HygieneStatusApplied {
		t.Fatalf("applied row mutated on sync: %+v", got)
	}
	if got, ok := s.GetOpportunity(opp2.ID); !ok || got.Status != shared.HygieneStatusDismissed {
		t.Fatalf("dismissed row mutated on sync: %+v", got)
	}
}

func TestStore_ConcurrentAccess(t *testing.T) {
	s := openTestStore(t)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			svc := fmt.Sprintf("svc-%d", i%2)
			chk := fmt.Sprintf("chk-%d", i)
			if _, err := s.SaveCheckConfig(shared.HygieneCheckConfig{
				Service: svc, CheckID: chk, Enabled: true, EverySeconds: 60,
			}); err != nil {
				t.Errorf("SaveCheckConfig: %v", err)
			}
			if _, err := s.SyncCheckOpportunities(svc, chk, "items", []shared.CleanupOpportunity{
				{Fingerprint: fmt.Sprintf("fp-%d", i), Summary: fmt.Sprintf("Opp %d", i)},
			}); err != nil {
				t.Errorf("SyncCheckOpportunities: %v", err)
			}
			_ = s.ListOpportunities(OpportunityFilter{})
			_ = s.PendingCountsByCheck()
		}()
	}
	wg.Wait()
	if got := len(s.ListCheckConfigs()); got != 8 {
		t.Fatalf("configs = %d, want 8", got)
	}
	if got := len(s.ListOpportunities(OpportunityFilter{})); got != 8 {
		t.Fatalf("opportunities = %d, want 8", got)
	}
}

func TestStore_UpsertOpportunityAndCorruptRows(t *testing.T) {
	s := openTestStore(t)
	// Upsert with caller ID, then second opportunity trying same ID with different fingerprint gets a fresh ID.
	first, err := s.UpsertOpportunity(shared.CleanupOpportunity{
		ID:            "shared-id",
		Service:       "svc",
		Kind:          "items",
		CheckID:       "chk",
		Fingerprint:   "fp-a",
		Summary:       "First",
		ActionPayload: map[string]any{"x": 1},
	})
	if err != nil || first.ID != "shared-id" {
		t.Fatalf("first = %+v err=%v", first, err)
	}
	second, err := s.UpsertOpportunity(shared.CleanupOpportunity{
		ID:          "shared-id",
		Service:     "svc",
		Kind:        "items",
		CheckID:     "chk",
		Fingerprint: "fp-b",
		Summary:     "Second",
	})
	if err != nil || second.ID == "" || second.ID == "shared-id" {
		t.Fatalf("second should get fresh id: %+v err=%v", second, err)
	}

	// Upserting same pending fingerprint updates it in place.
	updated, err := s.UpsertOpportunity(shared.CleanupOpportunity{
		Service:     "svc",
		Kind:        "items",
		CheckID:     "chk",
		Fingerprint: "fp-a",
		Summary:     "First updated",
		Reason:      "new reason",
	})
	if err != nil || updated.ID != first.ID || updated.Summary != "First updated" {
		t.Fatalf("updated = %+v err=%v", updated, err)
	}

	// Dismissing first, then upserting same fingerprint preserves dismissed state.
	if _, err := s.DismissOpportunity(first.ID); err != nil {
		t.Fatal(err)
	}
	preserved, err := s.UpsertOpportunity(shared.CleanupOpportunity{
		Service:     "svc",
		Kind:        "items",
		CheckID:     "chk",
		Fingerprint: "fp-a",
		Summary:     "Should not overwrite dismissed",
	})
	if err != nil || preserved.Status != shared.HygieneStatusDismissed || preserved.Summary != "First updated" {
		t.Fatalf("preserved = %+v err=%v", preserved, err)
	}

	// Status filter excludes non-matching rows; PendingCount edge cases.
	if s.PendingCount("", "chk") != 0 || s.PendingCount("svc", "") != 0 {
		t.Fatal("empty keys should return 0")
	}

	// Corrupt JSON row fails open on reads without crashing.
	if _, err := s.db.Exec(`INSERT INTO cleanup_opportunities (id, service, kind, check_id, fingerprint, status, summary, items_json, action_payload_json, detected_at, created_at, updated_at) VALUES ('bad-json', 'svc', 'items', 'chk', 'fp-bad', 'pending', 'Bad', '{not-json', '{}', '', '', '')`); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.GetOpportunity("bad-json"); ok {
		t.Fatal("corrupt JSON row should fail open on GetOpportunity")
	}
	// Corrupt config rules JSON also fails open on GetCheckConfig.
	if _, err := s.db.Exec(`INSERT INTO hygiene_check_configs (service, check_id, enabled, rules_json, every_seconds, created_at, updated_at) VALUES ('svc', 'bad-cfg', 1, '{not-json', 0, '', '')`); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.GetCheckConfig("svc", "bad-cfg"); ok {
		t.Fatal("corrupt config JSON should fail open")
	}
}
