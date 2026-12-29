package hygiene

import (
	"database/sql"
	"encoding/json"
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
		if _, err := s.ClaimOpportunityApplying("x", "rev"); !errors.Is(err, ErrStoreDisabled) {
			t.Fatalf("ClaimOpportunityApplying err = %v, want ErrStoreDisabled", err)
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
	if _, err := s.ClaimOpportunityApplying(appliedOpp.ID, appliedOpp.Revision); err != nil {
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
	if _, err := s.ClaimOpportunityApplying(opp.ID, opp.Revision); err != nil {
		t.Fatalf("apply start: %v", err)
	}
	if _, err := s.RestoreOpportunityPending(opp.ID); err != nil {
		t.Fatalf("restore pending: %v", err)
	}
	if _, err := s.RestoreOpportunityPending(opp.ID); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("restore from pending err = %v, want ErrInvalidTransition", err)
	}
	if _, err := s.ClaimOpportunityApplying(opp.ID, opp.Revision); err != nil {
		t.Fatalf("apply start 2: %v", err)
	}
	failed, err := s.MarkOpportunityFailed(opp.ID, "rate limited")
	if err != nil || failed.Status != shared.HygieneStatusFailed || failed.Error != "rate limited" {
		t.Fatalf("mark failed: %+v err=%v", failed, err)
	}
	if _, err := s.ClaimOpportunityApplying(opp.ID, failed.Revision); err != nil {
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
	if _, err := s.ClaimOpportunityApplying(opp.ID, applied.Revision); !errors.Is(err, ErrInvalidTransition) {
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

func TestStore_ClaimOpportunityApplying_RevisionSafety(t *testing.T) {
	s := openTestStore(t)
	if _, err := s.ClaimOpportunityApplying("missing", "rev"); !errors.Is(err, ErrOpportunityNotFound) {
		t.Fatalf("missing claim err = %v, want ErrOpportunityNotFound", err)
	}

	// Run 1 proposes "Merge B into A".
	r1, err := s.SyncCheckOpportunities("svc", "dup-payees", "records", []shared.CleanupOpportunity{
		{
			Fingerprint:   "fp-ab",
			Summary:       "Duplicate payees A and B",
			ActionLabel:   "Merge B into A",
			ActionPayload: map[string]any{"keeper_id": "A", "merge_ids": []string{"B"}},
		},
	})
	if err != nil || len(r1) != 1 {
		t.Fatalf("run 1 = %+v err=%v", r1, err)
	}
	opp1 := r1[0]
	if opp1.Revision == "" {
		t.Fatal("expected non-empty revision")
	}

	// Missing revision is refused.
	if _, err := s.ClaimOpportunityApplying(opp1.ID, ""); !errors.Is(err, ErrRevisionRequired) {
		t.Fatalf("empty revision err = %v, want ErrRevisionRequired", err)
	}

	// Run 2 swaps survivor: same fingerprint, same ID, different action and revision.
	r2, err := s.SyncCheckOpportunities("svc", "dup-payees", "records", []shared.CleanupOpportunity{
		{
			Fingerprint:   "fp-ab",
			Summary:       "Duplicate payees A and B",
			ActionLabel:   "Merge A into B",
			ActionPayload: map[string]any{"keeper_id": "B", "merge_ids": []string{"A"}},
		},
	})
	if err != nil || len(r2) != 1 {
		t.Fatalf("run 2 = %+v err=%v", r2, err)
	}
	opp2 := r2[0]
	if opp2.ID != opp1.ID || opp2.Fingerprint != opp1.Fingerprint {
		t.Fatalf("expected stable ID/fingerprint: %+v vs %+v", opp1, opp2)
	}
	if opp2.Revision == opp1.Revision {
		t.Fatalf("swapped survivor must change revision: %q", opp2.Revision)
	}

	// Claiming with stale revision from Run 1 fails atomically with ErrRevisionMismatch.
	if _, err := s.ClaimOpportunityApplying(opp1.ID, opp1.Revision); !errors.Is(err, ErrRevisionMismatch) {
		t.Fatalf("stale claim err = %v, want ErrRevisionMismatch", err)
	}
	if cur, ok := s.GetOpportunity(opp1.ID); !ok || cur.Status != shared.HygieneStatusPending {
		t.Fatalf("failed claim must leave row pending: %+v", cur)
	}

	// Tampering directly with action_payload_json in SQLite without updating revision is also caught!
	if _, err := s.db.Exec(`UPDATE cleanup_opportunities SET action_payload_json='{"keeper_id":"Z"}' WHERE id=?`, opp2.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimOpportunityApplying(opp2.ID, opp2.Revision); !errors.Is(err, ErrRevisionMismatch) {
		t.Fatalf("tampered payload claim err = %v, want ErrRevisionMismatch", err)
	}
	// Restore payload so revision matches again.
	if _, err := s.db.Exec(`UPDATE cleanup_opportunities SET action_payload_json='{"keeper_id":"B","merge_ids":["A"]}' WHERE id=?`, opp2.ID); err != nil {
		t.Fatal(err)
	}

	// Claiming with the current reviewed revision succeeds and is single-claim atomic.
	claimed, err := s.ClaimOpportunityApplying(opp2.ID, opp2.Revision)
	if err != nil {
		t.Fatalf("fresh claim: %v", err)
	}
	if claimed.Status != shared.HygieneStatusApplying || claimed.ActionPayload["keeper_id"] != "B" {
		t.Fatalf("claimed = %+v", claimed)
	}
	if _, err := s.ClaimOpportunityApplying(opp2.ID, opp2.Revision); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("concurrent second claim err = %v, want ErrInvalidTransition", err)
	}
}

func TestStore_ImmediateClaimWithNestedTypedPayload(t *testing.T) {
	s := openTestStore(t)
	type zA struct {
		Z string
		A string
	}
	type yX struct {
		Y int
		X int
	}

	// Sync an opportunity whose ActionPayload and Item.Extra contain nested
	// typed structs (declaration-ordered fields) and 64-bit integers (>2^53).
	synced, err := s.SyncCheckOpportunities("svc", "dup-payees", "records", []shared.CleanupOpportunity{
		{
			Fingerprint: "fp-typed",
			Summary:     "Typed payload merge",
			Items: []shared.HygieneItemRef{
				{
					ID:    "A",
					Label: "Alpha",
					Extra: map[string]any{"meta": zA{"mz", "ma"}, "big": int64(9007199254740993)},
				},
			},
			ActionLabel: "Apply typed merge",
			ActionPayload: map[string]any{
				"fix":       zA{"z", "a"},
				"nested":    []yX{{Y: 2, X: 1}},
				"preciseID": int64(9007199254740993),
			},
		},
	})
	if err != nil || len(synced) != 1 {
		t.Fatalf("sync = %+v err=%v", synced, err)
	}
	opp := synced[0]

	// Immediate claim with the exact ID and revision returned by sync MUST succeed.
	claimed, err := s.ClaimOpportunityApplying(opp.ID, opp.Revision)
	if err != nil {
		t.Fatalf("immediate claim with nested typed payload failed: %v", err)
	}
	if claimed.Status != shared.HygieneStatusApplying {
		t.Fatalf("claimed status = %q, want applying", claimed.Status)
	}
	// Numeric precision (>2^53) is preserved across the SQLite round-trip.
	gotNum, ok := claimed.ActionPayload["preciseID"].(json.Number)
	if !ok || gotNum.String() != "9007199254740993" {
		t.Fatalf("preciseID = %#v, want json.Number(9007199254740993)", claimed.ActionPayload["preciseID"])
	}
}

func TestStore_DetectionCannotSetReviewState(t *testing.T) {
	s := openTestStore(t)
	clock := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return clock }
	spoofedResolved := clock.Add(-2 * time.Hour)

	// Pre-populate one existing applied opportunity and one existing dismissed opportunity.
	appliedSeed, err := s.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc", Kind: "records", CheckID: "dup-payees", Fingerprint: "fp-applied", Summary: "Existing applied",
		ActionPayload: map[string]any{"keeper_id": "A"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimOpportunityApplying(appliedSeed.ID, appliedSeed.Revision); err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(time.Minute)
	appliedDone, err := s.MarkOpportunityApplied(appliedSeed.ID)
	if err != nil {
		t.Fatal(err)
	}

	dismissedSeed, err := s.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc", Kind: "records", CheckID: "dup-payees", Fingerprint: "fp-dismissed", Summary: "Existing dismissed",
	})
	if err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(time.Minute)
	dismissedDone, err := s.DismissOpportunity(dismissedSeed.ID)
	if err != nil {
		t.Fatal(err)
	}

	// Batch-sync returning spoofed statuses/errors/resolved_at on new and existing rows.
	clock = clock.Add(time.Minute)
	list, err := s.SyncCheckOpportunities("svc", "dup-payees", "records", []shared.CleanupOpportunity{
		{
			Fingerprint: "fp-new-applied", Summary: "New spoofed applied",
			Status: shared.HygieneStatusApplied, Error: "spoofed error", ResolvedAt: spoofedResolved,
		},
		{
			Fingerprint: "fp-new-applying", Summary: "New spoofed applying",
			Status: shared.HygieneStatusApplying, Error: "stuck", ResolvedAt: spoofedResolved,
		},
		{
			Fingerprint: "fp-new-dismissed", Summary: "New spoofed dismissed",
			Status: shared.HygieneStatusDismissed, Error: "ignored", ResolvedAt: spoofedResolved,
		},
		{
			Fingerprint: "fp-applied", Summary: "Re-detected applied",
			Status: shared.HygieneStatusPending, Error: "clear me", ResolvedAt: spoofedResolved,
		},
		{
			Fingerprint: "fp-dismissed", Summary: "Re-detected dismissed",
			Status: shared.HygieneStatusApplied, Error: "spoof", ResolvedAt: clock,
		},
	})
	if err != nil {
		t.Fatalf("SyncCheckOpportunities: %v", err)
	}
	byFP := map[string]shared.CleanupOpportunity{}
	for _, o := range list {
		byFP[o.Fingerprint] = o
	}

	// All new detections MUST initialize to pending with empty error and zero ResolvedAt.
	for _, fp := range []string{"fp-new-applied", "fp-new-applying", "fp-new-dismissed"} {
		got := byFP[fp]
		if got.Status != shared.HygieneStatusPending || got.Error != "" || !got.ResolvedAt.IsZero() || got.Revision == "" {
			t.Fatalf("new detection %s leaked caller review state: %+v", fp, got)
		}
	}
	// Existing applied and dismissed history stays intact (status, resolved_at, error).
	if got := byFP["fp-applied"]; got.Status != shared.HygieneStatusApplied || !got.ResolvedAt.Equal(appliedDone.ResolvedAt) || got.Error != "" {
		t.Fatalf("applied history mutated: %+v", got)
	}
	if got := byFP["fp-dismissed"]; got.Status != shared.HygieneStatusDismissed || !got.ResolvedAt.Equal(dismissedDone.ResolvedAt) || got.Error != "" {
		t.Fatalf("dismissed history mutated: %+v", got)
	}

	// Single UpsertOpportunity with spoofed status/error/resolved_at also initializes to pending.
	single, err := s.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc", Kind: "records", CheckID: "dup-payees", Fingerprint: "fp-single-spoof",
		Summary: "Single spoofed", Status: shared.HygieneStatusApplying, Error: "bad", ResolvedAt: spoofedResolved,
	})
	if err != nil {
		t.Fatalf("UpsertOpportunity: %v", err)
	}
	if single.Status != shared.HygieneStatusPending || single.Error != "" || !single.ResolvedAt.IsZero() || single.Revision == "" {
		t.Fatalf("single upsert leaked review state: %+v", single)
	}
}

func TestStore_MigratesLegacyRevisionColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
CREATE TABLE cleanup_opportunities (
  id TEXT PRIMARY KEY,
  service TEXT NOT NULL,
  kind TEXT NOT NULL,
  check_id TEXT NOT NULL,
  fingerprint TEXT NOT NULL,
  status TEXT NOT NULL DEFAULT 'pending',
  summary TEXT NOT NULL,
  reason TEXT NOT NULL DEFAULT '',
  action_label TEXT NOT NULL DEFAULT '',
  items_json TEXT NOT NULL DEFAULT '[]',
  action_payload_json TEXT NOT NULL DEFAULT '{}',
  error TEXT NOT NULL DEFAULT '',
  detected_at TEXT NOT NULL,
  resolved_at TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL,
  UNIQUE(service, check_id, fingerprint)
);
INSERT INTO cleanup_opportunities (
  id, service, kind, check_id, fingerprint, status, summary, action_label,
  items_json, action_payload_json, detected_at, resolved_at, created_at, updated_at
) VALUES (
  'legacy-1', 'svc', 'records', 'dup-payees', 'fp-leg', 'pending', 'Legacy item', 'Merge',
  '[]', '{"keeper_id":"A"}', '2026-12-01T00:00:00Z', '', '2026-12-01T00:00:00Z', '2026-12-01T00:00:00Z'
);`)
	if err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	s, err := OpenStore(nil, path)
	if err != nil {
		t.Fatalf("OpenStore legacy migration: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	opp, ok := s.GetOpportunity("legacy-1")
	if !ok || opp.Revision == "" {
		t.Fatalf("legacy row revision not backfilled: %+v ok=%v", opp, ok)
	}
	if _, err := s.ClaimOpportunityApplying("legacy-1", opp.Revision); err != nil {
		t.Fatalf("claim legacy row after backfill: %v", err)
	}
}

func TestStore_UpdateCheckLastJobAndRecordCheckError(t *testing.T) {
	s, err := OpenStore(nil, filepath.Join(t.TempDir(), "hygiene.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	ranAt := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	if _, err := s.RecordCheckRun("svc", "chk", ranAt, "", "job-1"); err != nil {
		t.Fatal(err)
	}
	// Updating last_job_id preserves LastRunAt and LastError.
	if err := s.UpdateCheckLastJob("svc", "chk", "job-2"); err != nil {
		t.Fatal(err)
	}
	cfg, ok := s.GetCheckConfig("svc", "chk")
	if !ok || cfg.LastJobID != "job-2" || !cfg.LastRunAt.Equal(ranAt) || cfg.LastError != "" {
		t.Fatalf("after UpdateCheckLastJob = %+v", cfg)
	}
	// Recording a transient error preserves LastRunAt while updating LastError and LastJobID.
	if err := s.RecordCheckError("svc", "chk", "429 rate limited", "job-2"); err != nil {
		t.Fatal(err)
	}
	cfg, ok = s.GetCheckConfig("svc", "chk")
	if !ok || cfg.LastError != "429 rate limited" || cfg.LastJobID != "job-2" || !cfg.LastRunAt.Equal(ranAt) {
		t.Fatalf("after RecordCheckError = %+v", cfg)
	}
	// Validation errors.
	if err := s.UpdateCheckLastJob("", "chk", "j"); err == nil {
		t.Fatal("expected error for missing service")
	}
	if err := s.RecordCheckError("svc", "", "err", "j"); err == nil {
		t.Fatal("expected error for missing check_id")
	}
	var nilStore *Store
	if !errors.Is(nilStore.UpdateCheckLastJob("s", "c", "j"), ErrStoreDisabled) {
		t.Fatal("disabled store UpdateCheckLastJob must return ErrStoreDisabled")
	}
	if !errors.Is(nilStore.RecordCheckError("s", "c", "e", "j"), ErrStoreDisabled) {
		t.Fatal("disabled store RecordCheckError must return ErrStoreDisabled")
	}
}

func TestStore_RecordOpportunityApplyingError(t *testing.T) {
	s, err := OpenStore(nil, filepath.Join(t.TempDir(), "hygiene.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	opp, err := s.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc", Kind: "records", CheckID: "dup", Fingerprint: "fp-1", Summary: "Dup",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Pending opportunity cannot record applying error.
	if _, err := s.RecordOpportunityApplyingError(opp.ID, "err"); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("pending RecordOpportunityApplyingError = %v, want ErrInvalidTransition", err)
	}
	claimed, err := s.ClaimOpportunityApplying(opp.ID, opp.Revision)
	if err != nil {
		t.Fatal(err)
	}
	updated, err := s.RecordOpportunityApplyingError(claimed.ID, "503 temporarily unavailable")
	if err != nil {
		t.Fatalf("RecordOpportunityApplyingError: %v", err)
	}
	if updated.Status != shared.HygieneStatusApplying || updated.Error != "503 temporarily unavailable" {
		t.Fatalf("updated = %+v", updated)
	}
	if _, err := s.RecordOpportunityApplyingError("missing", "err"); !errors.Is(err, ErrOpportunityNotFound) {
		t.Fatalf("missing = %v, want ErrOpportunityNotFound", err)
	}
	var nilStore *Store
	if _, err := nilStore.RecordOpportunityApplyingError(opp.ID, "err"); !errors.Is(err, ErrStoreDisabled) {
		t.Fatalf("nil store = %v, want ErrStoreDisabled", err)
	}
}

func TestStore_CrashRecoveryDecodesPayloadsAndProtectsApplyingRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hygiene-recovery.db")
	s, err := OpenStore(nil, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	// Disabled and nil-callback guards on RecoverOrphanedApplying.
	disabled, err := OpenStore(nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := disabled.RecoverOrphanedApplying(func(shared.CleanupOpportunity, string, string) bool { return false }); !errors.Is(err, ErrStoreDisabled) {
		t.Fatalf("disabled RecoverOrphanedApplying = %v, want ErrStoreDisabled", err)
	}
	if n, err := s.RecoverOrphanedApplying(nil); err != nil || n != 0 {
		t.Fatalf("nil hasActiveJob = (%d, %v), want (0, nil)", n, err)
	}

	// Upsert an opportunity with non-empty Items and ActionPayload, then claim it (applying).
	opp, err := s.UpsertOpportunity(shared.CleanupOpportunity{
		Service:       "ynab",
		Kind:          "transactions",
		CheckID:       "duplicate-payees",
		Fingerprint:   "fp-recover-1",
		Summary:       "Merge payees",
		Items:         []shared.HygieneItemRef{{ID: "p1", Label: "Coffee"}, {ID: "p2", Label: "Coffee Dup"}},
		ActionPayload: map[string]any{"plan_id": "plan-1", "canonical_id": "p1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := s.ClaimOpportunityApplyingWithPayload(opp.ID, opp.Revision, map[string]any{
		"plan_id": "plan-1", "canonical_id": "p1", "custom": "yes",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Re-detecting via SyncCheckOpportunities must NOT clobber an in-flight applying row!
	// (Its fingerprint is absent from detected -> must remain applying, not disappear or become resolved.)
	if _, err := s.SyncCheckOpportunities("ynab", "duplicate-payees", "transactions", []shared.CleanupOpportunity{}); err != nil {
		t.Fatalf("SyncCheckOpportunities: %v", err)
	}
	afterScan, ok := s.GetOpportunity(claimed.ID)
	if !ok || afterScan.Status != shared.HygieneStatusApplying {
		t.Fatalf("applying opp after re-scan = (%+v, %v), must remain applying", afterScan, ok)
	}

	// RecoverOrphanedApplying decodes non-empty Items and ActionPayload before passing to hasActiveJob.
	var seenItems, seenPayload bool
	recovered, err := s.RecoverOrphanedApplying(func(o shared.CleanupOpportunity, rev, jobID string) bool {
		if len(o.Items) == 2 && o.ActionPayload["custom"] == "yes" {
			seenItems = true
			seenPayload = true
		}
		return false // simulate orphan (no active job)
	})
	if err != nil || recovered != 1 || !seenItems || !seenPayload {
		t.Fatalf("RecoverOrphanedApplying = (n=%d, items=%v, payload=%v, err=%v)", recovered, seenItems, seenPayload, err)
	}
	// Second call with zero orphans returns (0, nil).
	if n, err := s.RecoverOrphanedApplying(func(shared.CleanupOpportunity, string, string) bool { return false }); err != nil || n != 0 {
		t.Fatalf("second RecoverOrphanedApplying = (%d, %v), want (0, nil)", n, err)
	}

	// Unknown ID and disabled store error contracts on RestorePending / MarkApplied / MarkFailed / GetApproval.
	if _, err := s.RestoreOpportunityPending("missing"); !errors.Is(err, ErrOpportunityNotFound) {
		t.Fatalf("RestoreOpportunityPending missing = %v", err)
	}
	if _, err := s.MarkOpportunityApplied("missing"); !errors.Is(err, ErrOpportunityNotFound) {
		t.Fatalf("MarkOpportunityApplied missing = %v", err)
	}
	if _, err := s.MarkOpportunityFailed("missing", "err"); !errors.Is(err, ErrOpportunityNotFound) {
		t.Fatalf("MarkOpportunityFailed missing = %v", err)
	}
	if _, _, ok := s.GetOpportunityApproval("missing"); ok {
		t.Fatal("GetOpportunityApproval missing must return false")
	}
	if _, _, ok := disabled.GetOpportunityApproval("any"); ok {
		t.Fatal("GetOpportunityApproval disabled must return false")
	}
	if _, err := disabled.RestoreOpportunityPending("x"); !errors.Is(err, ErrStoreDisabled) {
		t.Fatalf("disabled RestorePending = %v", err)
	}
	if _, err := disabled.MarkOpportunityApplied("x"); !errors.Is(err, ErrStoreDisabled) {
		t.Fatalf("disabled MarkApplied = %v", err)
	}
	if _, err := disabled.MarkOpportunityFailed("x", "e"); !errors.Is(err, ErrStoreDisabled) {
		t.Fatalf("disabled MarkFailed = %v", err)
	}
}

func TestStore_ApprovalMetadataAndOrphanRecovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hygiene.db")
	s, err := OpenStore(nil, path)
	if err != nil {
		t.Fatal(err)
	}

	opp1, err := s.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc", Kind: "records", CheckID: "dup", Fingerprint: "fp-1", Summary: "One",
	})
	if err != nil {
		t.Fatal(err)
	}
	opp2, err := s.UpsertOpportunity(shared.CleanupOpportunity{
		Service: "svc", Kind: "records", CheckID: "dup", Fingerprint: "fp-2", Summary: "Two",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Claim both -> approved_revision persisted.
	if _, err := s.ClaimOpportunityApplying(opp1.ID, opp1.Revision); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimOpportunityApplying(opp2.ID, opp2.Revision); err != nil {
		t.Fatal(err)
	}
	if err := s.SetOpportunityApprovedJobID(opp2.ID, "job-22"); err != nil {
		t.Fatal(err)
	}
	rev1, job1, ok1 := s.GetOpportunityApproval(opp1.ID)
	rev2, job2, ok2 := s.GetOpportunityApproval(opp2.ID)
	if !ok1 || rev1 != opp1.Revision || job1 != "" {
		t.Fatalf("opp1 approval = (%q,%q,%v)", rev1, job1, ok1)
	}
	if !ok2 || rev2 != opp2.Revision || job2 != "job-22" {
		t.Fatalf("opp2 approval = (%q,%q,%v)", rev2, job2, ok2)
	}

	// Close and reopen store to verify durability across restart.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenStore(nil, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })

	// RecoverOrphanedApplying keeps opp2 (active job-22) and restores opp1 (no job) to pending.
	recovered, err := reopened.RecoverOrphanedApplying(func(opp shared.CleanupOpportunity, approvedRev, approvedJobID string) bool {
		return opp.ID == opp2.ID && approvedRev == opp2.Revision && approvedJobID == "job-22"
	})
	if err != nil || recovered != 1 {
		t.Fatalf("RecoverOrphanedApplying = (%d,%v), want (1,nil)", recovered, err)
	}
	cur1, _ := reopened.GetOpportunity(opp1.ID)
	cur2, _ := reopened.GetOpportunity(opp2.ID)
	if cur1.Status != shared.HygieneStatusPending || cur2.Status != shared.HygieneStatusApplying {
		t.Fatalf("after recovery: opp1=%s opp2=%s", cur1.Status, cur2.Status)
	}
	if rev, job, _ := reopened.GetOpportunityApproval(opp1.ID); rev != "" || job != "" {
		t.Fatalf("restored opp1 approval metadata must be cleared: (%q,%q)", rev, job)
	}
	if rev, job, _ := reopened.GetOpportunityApproval(opp2.ID); rev != opp2.Revision || job != "job-22" {
		t.Fatalf("active opp2 approval metadata changed: (%q,%q)", rev, job)
	}
}

func TestStore_ClaimOpportunityApplyingWithPayload_UpdatesRevisionAtomically(t *testing.T) {
	s := openTestStore(t)
	opp, err := s.UpsertOpportunity(shared.CleanupOpportunity{
		Service:       "svc",
		Kind:          "records",
		CheckID:       "dup",
		Fingerprint:   "fp-custom-name",
		Summary:       "Merge duplicates",
		ActionPayload: map[string]any{"keeper_id": "k1", "merge_ids": []string{"d1"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Stale revision must fail with ErrRevisionMismatch and leave payload/status untouched.
	if _, err := s.ClaimOpportunityApplyingWithPayload(opp.ID, "stale-rev", map[string]any{
		"keeper_id":                           "k1",
		shared.HygieneCanonicalDisplayNameKey: "Clean Name",
	}); !errors.Is(err, ErrRevisionMismatch) {
		t.Fatalf("stale claim err = %v, want ErrRevisionMismatch", err)
	}

	// Valid reviewed revision atomically folds custom payload into action_payload, revision, and approved_revision.
	updatedPayload := shared.CloneHygieneMap(opp.ActionPayload)
	updatedPayload[shared.HygieneCanonicalDisplayNameKey] = "Clean Name"
	claimed, err := s.ClaimOpportunityApplyingWithPayload(opp.ID, opp.Revision, updatedPayload)
	if err != nil {
		t.Fatalf("ClaimOpportunityApplyingWithPayload: %v", err)
	}
	if claimed.Status != shared.HygieneStatusApplying {
		t.Fatalf("status = %q, want applying", claimed.Status)
	}
	if claimed.Revision == opp.Revision {
		t.Fatalf("expected revision to update when payload changes, got %q", claimed.Revision)
	}
	if got := claimed.ActionPayload[shared.HygieneCanonicalDisplayNameKey]; got != "Clean Name" {
		t.Fatalf("action_payload[%q] = %#v", shared.HygieneCanonicalDisplayNameKey, got)
	}
	approvedRev, _, ok := s.GetOpportunityApproval(claimed.ID)
	if !ok || approvedRev != claimed.Revision {
		t.Fatalf("approved_revision = (%q,%v), want %q", approvedRev, ok, claimed.Revision)
	}
	if shared.HygieneOpportunityRevision(claimed) != claimed.Revision {
		t.Fatalf("persisted revision mismatch: computed=%q stored=%q", shared.HygieneOpportunityRevision(claimed), claimed.Revision)
	}
}
